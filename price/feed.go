package price

import (
	"fmt"
	"math/rand"
	"slices"

	"github.com/jinxue-jay/perp-engine/fixed"
)

// FeedSource 是模拟行情源里的一个现货"交易所"。
type FeedSource struct {
	Name   string // 来源名，不能重复
	Weight int64  // 权重，原样放进 Quote
	Noise  int64  // 噪声幅度（1e-8）：每次报价 = 真实价格 × (1 + u)，u 在 [−Noise, +Noise] 里均匀随机
}

// EventKind 是剧本里事件的种类。
type EventKind int

const (
	Move    EventKind = iota // 暴涨暴跌：真实价格在 [At, At+Duration] 里线性地变动 Change；Duration 为 0 时在 At 一下子跳过去
	Halt                     // 某个来源停更：[At, At+Duration) 里它不报价，最新报价（连同时间）停在停更前
	Distort                  // 某个来源报离谱的价格：[At, At+Duration) 里它的报价再乘 (1 + Change)
)

// Event 是剧本里的一个事件。
type Event struct {
	Kind     EventKind
	At       int64  // 开始时间，毫秒
	Duration int64  // 持续多久，毫秒。Move 可以是 0（瞬间跳过去），Halt、Distort 必须 > 0
	Source   string // Halt、Distort：哪个来源
	Change   int64  // Move：涨跌多少（1e-8，跌 20% 写成 −20_000_000）；Distort：报价偏离多少。必须大于 −100%
}

// FeedConfig 是模拟行情源的配置。配置不对时 NewFeed 会 panic：这是写剧本的人的错。
type FeedConfig struct {
	Seed       int64        // 随机种子：配置（包括种子）一样，生成的序列就完全一样
	Start      int64        // 第一步的时间，毫秒
	Step       int64        // 每一步走多少毫秒，比如 1000
	StartPrice int64        // 起始的真实价格，tick
	Volatility int64        // 随机游走每一步的最大幅度（1e-8）：价格 × (1 + u)，u 在 [−Volatility, +Volatility] 里均匀随机
	Sources    []FeedSource // 至少一个
	Script     []Event      // 剧本，可以为空
}

// FeedTick 是模拟行情源走一步的输出。
type FeedTick struct {
	Time   int64   // 这一步的时间
	Fair   int64   // 这一步的真实价格：随机游走 × 剧本里的涨跌。各个来源在它附近报价
	Quotes []Quote // 各个来源的最新报价，顺序和 Sources 一样。停更的来源还是停更前的报价和时间；一次都没报过价的不出现
}

// Feed 是模拟行情源：几个现货"交易所"围绕同一个真实价格报价，给模拟器和测试用。
//
// 真实价格 = 随机游走 × 剧本里 Move 事件的系数；每个来源在真实价格上加一点自己的噪声。
// 剧本还可以让某个来源停更（Halt）、报出离谱的价格（Distort），用来触发指数价格的过滤。
//
// 完全确定：随机数只来自 Seed，并且全部整数运算（浮点数在不同的 CPU 上可能差最后一位，整数不会）。
// 每一步每个来源都抽一次噪声，停更的来源也抽：这样一个来源停不停更，不会打乱别的来源的随机数。
type Feed struct {
	cfg  FeedConfig
	rng  *rand.Rand
	step int64   // 已经走了几步
	walk int64   // 随机游走的价格，tick
	last []Quote // 每个来源的最新报价，下标和 cfg.Sources 一样
	has  []bool  // 这个来源报过价没有
}

// NewFeed 按配置创建模拟行情源。配置不对时 panic。
func NewFeed(cfg FeedConfig) *Feed {
	cfg.validate()
	cfg.Sources = slices.Clone(cfg.Sources) // 复制一份，调用方之后改自己的切片不影响这里
	cfg.Script = slices.Clone(cfg.Script)
	return &Feed{
		cfg:  cfg,
		rng:  rand.New(rand.NewSource(cfg.Seed)),
		walk: cfg.StartPrice,
		last: make([]Quote, len(cfg.Sources)),
		has:  make([]bool, len(cfg.Sources)),
	}
}

// Next 走一步：第一次调用返回 Start 时刻的报价，之后每次往后走 Step 毫秒。
func (f *Feed) Next() FeedTick {
	if f.step > 0 {
		f.walk = scale(f.walk, f.uniform(f.cfg.Volatility)) // 随机游走：价格 × (1 + u)
	}
	now := f.cfg.Start + fixed.Mul(f.step, f.cfg.Step)
	f.step++

	fair := f.fair(now)
	for i, s := range f.cfg.Sources {
		noise := f.uniform(s.Noise) // 停更的来源也抽，见 Feed 的注释
		if f.halted(s.Name, now) {
			continue
		}
		p := scale(fair, noise)
		for _, e := range f.cfg.Script {
			if e.Kind == Distort && e.Source == s.Name && e.during(now) {
				p = scale(p, e.Change)
			}
		}
		f.last[i] = Quote{Source: s.Name, Price: p, Weight: s.Weight, Time: now}
		f.has[i] = true
	}

	tick := FeedTick{Time: now, Fair: fair}
	for i, q := range f.last {
		if f.has[i] {
			tick.Quotes = append(tick.Quotes, q)
		}
	}
	return tick
}

// fair 返回 now 时刻的真实价格：随机游走 × 每个已经开始的 Move 事件的系数。
// 一个 Move 事件的系数在 At 之前是 1，在 [At, At+Duration] 里从 1 线性变到 1 + Change，之后一直是 1 + Change。
func (f *Feed) fair(now int64) int64 {
	p := f.walk
	for _, e := range f.cfg.Script {
		if e.Kind != Move || now < e.At {
			continue
		}
		change := e.Change
		if now < e.At+e.Duration { // 还在变动中：按经过的时间占的比例
			change = fixed.MulDiv(e.Change, now-e.At, e.Duration, fixed.Round)
		}
		p = scale(p, change)
	}
	return p
}

// halted 判断来源 name 在 now 时刻是不是停更了。
func (f *Feed) halted(name string, now int64) bool {
	for _, e := range f.cfg.Script {
		if e.Kind == Halt && e.Source == name && e.during(now) {
			return true
		}
	}
	return false
}

// uniform 返回 [−a, a] 里均匀随机的整数。a 为 0 时也抽一次随机数，保证每一步抽的次数固定。
func (f *Feed) uniform(a int64) int64 { return f.rng.Int63n(2*a+1) - a }

// during 判断 now 在不在 [At, At+Duration) 里。
func (e Event) during(now int64) bool { return now >= e.At && now < e.At+e.Duration }

// scale 返回 p × (1 + r)，r 的单位是 1e-8，四舍五入到 tick，最低 1 个 tick（价格不能是 0）。
func scale(p, r int64) int64 {
	return max(1, fixed.MulDiv(p, fixed.RateScale+r, fixed.RateScale, fixed.Round))
}

func (cfg FeedConfig) validate() {
	check := func(ok bool, format string, args ...any) {
		if !ok {
			panic(fmt.Sprintf("price: 模拟行情源的配置不对："+format, args...))
		}
	}
	check(cfg.Step > 0, "Step 必须大于 0，实际是 %d", cfg.Step)
	check(cfg.StartPrice > 0, "StartPrice 必须大于 0，实际是 %d", cfg.StartPrice)
	check(cfg.Volatility >= 0 && cfg.Volatility < fixed.RateScale, "Volatility 必须在 [0, 100%%) 里，实际是 %d", cfg.Volatility)
	check(len(cfg.Sources) > 0, "至少要有一个来源")
	names := make(map[string]bool)
	for _, s := range cfg.Sources {
		check(s.Name != "" && !names[s.Name], "来源名不能为空、不能重复：%q", s.Name)
		names[s.Name] = true
		check(s.Weight > 0, "来源 %q 的权重必须大于 0，实际是 %d", s.Name, s.Weight)
		check(s.Noise >= 0 && s.Noise < fixed.RateScale, "来源 %q 的 Noise 必须在 [0, 100%%) 里，实际是 %d", s.Name, s.Noise)
	}
	for i, e := range cfg.Script {
		check(e.Change > -fixed.RateScale, "第 %d 个事件的 Change 必须大于 −100%%，实际是 %d", i, e.Change)
		switch e.Kind {
		case Move:
			check(e.Duration >= 0, "第 %d 个事件（Move）的 Duration 不能是负数", i)
		case Halt, Distort:
			check(names[e.Source], "第 %d 个事件的来源 %q 不存在", i, e.Source)
			check(e.Duration > 0, "第 %d 个事件（Halt、Distort）的 Duration 必须大于 0", i)
		default:
			check(false, "第 %d 个事件的种类 %d 不认识", i, e.Kind)
		}
	}
}
