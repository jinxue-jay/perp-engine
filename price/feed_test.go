package price_test

import (
	"reflect"
	"slices"
	"testing"

	"github.com/jinxue-jay/perp-engine/fixed"
	"github.com/jinxue-jay/perp-engine/price"
)

// ---------- 模拟行情源 ----------

var feedStart = utc("2026-11-08 00:00:00")

// scenario 是一个有停更、离谱报价、暴跌的剧本，每秒一步：
//   - 第 3 分钟起 okx 停更 1 分钟；
//   - 第 5 分钟起 kraken 报高 10%，持续 1 分钟；
//   - 第 10 分钟起 5 分钟里跌 20%。
func scenario(seed int64) price.FeedConfig {
	return price.FeedConfig{
		Seed:       seed,
		Start:      feedStart,
		Step:       second,
		StartPrice: btc("50,000"),
		Volatility: pct("0.02"),
		Sources: []price.FeedSource{
			{Name: "binance", Weight: 40, Noise: pct("0.005")},
			{Name: "okx", Weight: 30, Noise: pct("0.005")},
			{Name: "coinbase", Weight: 20, Noise: pct("0.01")},
			{Name: "kraken", Weight: 10, Noise: pct("0.01")},
		},
		Script: []price.Event{
			{Kind: price.Halt, Source: "okx", At: feedStart + 3*minute, Duration: minute},
			{Kind: price.Distort, Source: "kraken", At: feedStart + 5*minute, Duration: minute, Change: pct("10")},
			{Kind: price.Move, At: feedStart + 10*minute, Duration: 5 * minute, Change: pct("-20")},
		},
	}
}

func run(cfg price.FeedConfig, steps int) []price.FeedTick {
	feed := price.NewFeed(cfg)
	ticks := make([]price.FeedTick, steps)
	for i := range ticks {
		ticks[i] = feed.Next()
	}
	return ticks
}

// near 判断 a 和 b 的差不超过 b 的 tol（1e-8）。
func near(a, b, tol int64) bool {
	d := a - b
	if d < 0 {
		d = -d
	}
	return d <= fixed.MulDiv(b, tol, fixed.RateScale, fixed.Ceil)
}

// 同一个种子两次生成的序列完全一样；换一个种子就不一样。
func TestFeed_SameSeedSameSequence(t *testing.T) {
	a, b := run(scenario(42), 20*60), run(scenario(42), 20*60)
	if !reflect.DeepEqual(a, b) {
		t.Fatal("同一个种子，两次生成的序列不一样")
	}
	if reflect.DeepEqual(a, run(scenario(43), 20*60)) {
		t.Error("换了种子，序列应该不一样")
	}
}

// 第一步是 Start 时刻，之后每步往后走 Step 毫秒；没有停更时，每个来源每一步都报价。
func TestFeed_Steps(t *testing.T) {
	for i, tick := range run(scenario(1), 3) {
		want := feedStart + int64(i)*second
		if tick.Time != want || len(tick.Quotes) != 4 {
			t.Fatalf("第 %d 步：时间 %d、%d 个报价，应该是 %d、4 个", i, tick.Time, len(tick.Quotes), want)
		}
		for _, q := range tick.Quotes {
			if q.Time != want {
				t.Errorf("第 %d 步：%s 的报价时间是 %d，应该是 %d", i, q.Source, q.Time, want)
			}
		}
	}
}

// 没有随机性（Volatility、Noise 都是 0）时可以精确检查剧本：从第 1 分钟起 5 分钟里跌 20%，
// 走到 1/10 跌 2%，走到一半跌 10%，走完跌 20%，之后保持；第 8 分钟一下子涨 10%：40,000 → 44,000。
func TestFeed_MoveWithoutRandomness(t *testing.T) {
	feed := price.NewFeed(price.FeedConfig{
		Seed:       1,
		Start:      feedStart,
		Step:       30 * second,
		StartPrice: btc("50,000"),
		Sources:    []price.FeedSource{{Name: "a", Weight: 1}},
		Script: []price.Event{
			{Kind: price.Move, At: feedStart + minute, Duration: 5 * minute, Change: pct("-20")},
			{Kind: price.Move, At: feedStart + 8*minute, Change: pct("10")}, // Duration 为 0：一下子跳过去
		},
	})
	want := map[int64]string{ // 经过的时间 → 真实价格
		0:                    "50,000",
		minute:               "50,000",
		minute + 30*second:   "49,000",
		3*minute + 30*second: "45,000",
		6 * minute:           "40,000",
		7*minute + 30*second: "40,000",
		8 * minute:           "44,000",
		9 * minute:           "44,000",
	}
	for range 19 { // 0 到 9 分钟，每 30 秒一步
		tick := feed.Next()
		elapsed := tick.Time - feedStart
		if w, ok := want[elapsed]; ok && tick.Fair != btc(w) {
			t.Errorf("第 %d 秒：真实价格 %s，应该是 %s", elapsed/second, fmtBTC(tick.Fair), w)
		}
		if tick.Quotes[0].Price != tick.Fair {
			t.Errorf("第 %d 秒：没有噪声时报价 %s 应该等于真实价格 %s", elapsed/second, fmtBTC(tick.Quotes[0].Price), fmtBTC(tick.Fair))
		}
	}
}

// 停更：okx 从第 3 分钟起停 1 分钟。停更期间它的报价连同时间都停在 2:59；
// 停了正好 10 秒时还算新鲜，再往后指数就把它当过期的丢掉；第 4 分钟起恢复报价。
func TestFeed_Halt(t *testing.T) {
	feed := price.NewFeed(scenario(1))
	var frozen price.Quote
	stale := 0
	for range 5 * 60 {
		tick := feed.Next()
		elapsed := tick.Time - feedStart
		okx := tick.Quotes[1]
		res := price.Index(tick.Quotes, tick.Time)
		switch {
		case elapsed < 3*minute:
			frozen = okx
			if okx.Time != tick.Time {
				t.Fatalf("第 %d 秒：okx 还没停更，报价时间应该是现在", elapsed/second)
			}
		case elapsed < 4*minute:
			if okx != frozen {
				t.Fatalf("第 %d 秒：停更期间 okx 的报价应该停在 %+v，实际 %+v", elapsed/second, frozen, okx)
			}
			gotStale := res.Sources[1].Verdict == price.Stale
			if wantStale := tick.Time-frozen.Time > price.StaleAfter; gotStale != wantStale {
				t.Fatalf("第 %d 秒：okx 停更了 %d 毫秒，过期 = %v，应该是 %v", elapsed/second, tick.Time-frozen.Time, gotStale, wantStale)
			}
			if gotStale {
				stale++
			}
		default:
			if okx.Time != tick.Time {
				t.Fatalf("第 %d 秒：okx 应该恢复报价了", elapsed/second)
			}
		}
		if !res.OK {
			t.Fatalf("第 %d 秒：只停了一个来源，指数应该照常算出来", elapsed/second)
		}
	}
	if stale != 50 { // 3:10 到 3:59，okx 的报价停在 2:59
		t.Errorf("okx 应该有 50 秒被当成过期，实际 %d 秒", stale)
	}
}

// 报离谱的价格：kraken 第 5 分钟起的 1 分钟里报高 10%。指数把它当偏离丢掉，指数照样贴着真实价格；前后都正常。
func TestFeed_Distort(t *testing.T) {
	ticks := run(scenario(1), 7*60)
	for _, tick := range ticks[4*60+30:] { // 从 4:30 开始看，那时 okx 已经恢复报价
		elapsed := tick.Time - feedStart
		res := price.Index(tick.Quotes, tick.Time)
		distorted := elapsed >= 5*minute && elapsed < 6*minute
		if got := res.Sources[3].Verdict; (got == price.Outlier) != distorted {
			t.Fatalf("第 %d 秒：kraken 的结局是 %v，报价 %s，真实价格 %s", elapsed/second, got, fmtBTC(tick.Quotes[3].Price), fmtBTC(tick.Fair))
		}
		if !res.OK || !near(res.Price, tick.Fair, pct("0.02")) {
			t.Fatalf("第 %d 秒：指数 %s 离真实价格 %s 太远", elapsed/second, fmtBTC(res.Price), fmtBTC(tick.Fair))
		}
	}
}

// 每个来源的报价都在 真实价格 × (1 ± 噪声) 之内，并且噪声确实加上了。
func TestFeed_NoiseWithinBounds(t *testing.T) {
	cfg := scenario(7)
	cfg.Script = nil
	noise := make(map[string]int64)
	for _, s := range cfg.Sources {
		noise[s.Name] = s.Noise
	}
	differs := 0
	for _, tick := range run(cfg, 3_600) {
		for _, q := range tick.Quotes {
			if !near(q.Price, tick.Fair, noise[q.Source]) {
				t.Fatalf("%s 报 %s，离真实价格 %s 超过了噪声 %s", q.Source, fmtBTC(q.Price), fmtBTC(tick.Fair), fmtPct(noise[q.Source]))
			}
			if q.Price != tick.Fair {
				differs++
			}
		}
	}
	if differs < 3_600 {
		t.Errorf("一小时 4 个来源只有 %d 个报价和真实价格不一样，噪声好像没加上", differs)
	}
}

// 一个来源停不停更，不影响别的来源：把剧本里 okx 的停更去掉，真实价格和其他来源的报价完全一样。
func TestFeed_HaltDoesNotDisturbOthers(t *testing.T) {
	without := scenario(9)
	without.Script = slices.DeleteFunc(without.Script, func(e price.Event) bool { return e.Kind == price.Halt })
	a, b := run(scenario(9), 6*60), run(without, 6*60)
	for i := range a {
		if a[i].Fair != b[i].Fair {
			t.Fatalf("第 %d 步：真实价格不一样", i)
		}
		for j, q := range a[i].Quotes {
			if q.Source != "okx" && q != b[i].Quotes[j] {
				t.Fatalf("第 %d 步：%s 的报价不一样：%+v 和 %+v", i, q.Source, q, b[i].Quotes[j])
			}
		}
	}
}

// 剧本开始时就停更的来源，一次都没报过价，不出现在报价里。
func TestFeed_HaltedFromStart(t *testing.T) {
	cfg := scenario(1)
	cfg.Script = []price.Event{{Kind: price.Halt, Source: "okx", At: feedStart, Duration: 2 * second}}
	ticks := run(cfg, 3)
	for i, want := range []int{3, 3, 4} {
		if got := len(ticks[i].Quotes); got != want {
			t.Errorf("第 %d 步：%d 个报价，应该是 %d 个", i, got, want)
		}
	}
}

// 配置不对时 NewFeed panic：这是写剧本的人的错，越早发现越好。
func TestNewFeed_RejectsBadConfig(t *testing.T) {
	for name, mutate := range map[string]func(*price.FeedConfig){
		"Step 是 0":    func(c *price.FeedConfig) { c.Step = 0 },
		"起始价格是 0":     func(c *price.FeedConfig) { c.StartPrice = 0 },
		"波动是负数":       func(c *price.FeedConfig) { c.Volatility = -1 },
		"没有来源":        func(c *price.FeedConfig) { c.Sources = nil },
		"来源没有名字":      func(c *price.FeedConfig) { c.Sources[0].Name = "" },
		"来源重名":        func(c *price.FeedConfig) { c.Sources[1].Name = c.Sources[0].Name },
		"权重是 0":       func(c *price.FeedConfig) { c.Sources[0].Weight = 0 },
		"噪声是负数":       func(c *price.FeedConfig) { c.Sources[0].Noise = -1 },
		"停更的来源不存在":    func(c *price.FeedConfig) { c.Script[0].Source = "nobody" },
		"停更的时长是 0":    func(c *price.FeedConfig) { c.Script[0].Duration = 0 },
		"Move 的时长是负数": func(c *price.FeedConfig) { c.Script[2].Duration = -1 },
		"跌 100%":      func(c *price.FeedConfig) { c.Script[2].Change = pct("-100") },
		"不认识的事件种类":    func(c *price.FeedConfig) { c.Script[0].Kind = price.EventKind(9) },
	} {
		cfg := scenario(1)
		mutate(&cfg)
		mustPanic(t, name, func() { price.NewFeed(cfg) })
	}
}
