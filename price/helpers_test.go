package price_test

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jinxue-jay/perp-engine/price"
)

// 测试里的价格都按 BTC-USDT-PERP 写：tick 是 0.1，50,000.0 就是 500,000 个 tick。
// 下面几个小函数把人读得懂的写法换成整数，让测试读起来像设计.md 里的例子。

const (
	second int64 = 1000
	minute       = 60 * second
)

// t0 是指数价格测试里的"现在"。报价的时间都写成"离 t0 多少毫秒"。
var t0 = utc("2026-11-08 12:00:00")

// btc 把 BTC 价格换成 tick 数：btc("50,002.5") == 500_025，btc("-2.4") == -24。
func btc(s string) int64 { return parseDecimal(s, 1) }

// btcCap 是 BTC 的资金费率上限 0.30%（engine.SymbolConfig.FundingRateCap；price 包不依赖引擎，这里直接写数字）。
const btcCap = 300_000

// pct 把百分数换成 1e-8 单位的比率：pct("0.01") == 10_000（0.01%），pct("-0.75") == -750_000。
func pct(s string) int64 { return parseDecimal(s, 6) }

// utc 把 UTC 时间换成毫秒：utc("2026-11-08 07:59:59.999")。
func utc(s string) int64 {
	t, err := time.Parse("2006-01-02 15:04:05", s) // 解析时，秒后面可以带小数
	if err != nil {
		panic(err)
	}
	return t.UnixMilli()
}

// parseDecimal 把十进制字符串（可以带千分位逗号和负号）换成以 10^-decimals 为单位的整数。
func parseDecimal(s string, decimals int) int64 {
	str := strings.ReplaceAll(s, ",", "")
	neg := strings.HasPrefix(str, "-")
	str = strings.TrimPrefix(str, "-")
	whole, frac, _ := strings.Cut(str, ".")
	if len(frac) > decimals {
		panic(fmt.Sprintf("%q 的小数位太多", s))
	}
	v, err := strconv.ParseInt(whole+frac+strings.Repeat("0", decimals-len(frac)), 10, 64)
	if err != nil {
		panic(fmt.Sprintf("%q 不是数字：%v", s, err))
	}
	if neg {
		return -v
	}
	return v
}

// fmtBTC 把 tick 数写回 BTC 价格，出错时打印得好读一些：fmtBTC(500_025) == "50002.5"。
func fmtBTC(v int64) string { return formatDecimal(v, 1) }

// fmtPct 把 1e-8 单位的比率写成百分数：fmtPct(40_000) == "0.040000%"。
func fmtPct(v int64) string { return formatDecimal(v, 6) + "%" }

func formatDecimal(v int64, decimals int) string {
	sign := ""
	if v < 0 {
		sign, v = "-", -v
	}
	s := strconv.FormatInt(v, 10)
	if len(s) <= decimals {
		s = strings.Repeat("0", decimals-len(s)+1) + s
	}
	return sign + s[:len(s)-decimals] + "." + s[len(s)-decimals:]
}

// quote 造一个报价：age 是报价比 t0 早多少毫秒，负数表示时间戳在 t0 之后。
func quote(source, p string, weight, age int64) price.Quote {
	return price.Quote{Source: source, Price: btc(p), Weight: weight, Time: t0 - age}
}

// wantIndex 检查指数算出来了、等于 want，并且各个来源的结局依次是 verdicts。
func wantIndex(t *testing.T, res price.IndexResult, want string, verdicts ...price.Verdict) {
	t.Helper()
	if !res.OK || res.Price != btc(want) {
		t.Errorf("指数 = %s（OK=%v），应该是 %s", fmtBTC(res.Price), res.OK, want)
	}
	wantVerdicts(t, res, verdicts...)
}

// wantNoUpdate 检查这次不更新指数（OK 为 false，Price 为 0），并且各个来源的结局依次是 verdicts。
func wantNoUpdate(t *testing.T, res price.IndexResult, verdicts ...price.Verdict) {
	t.Helper()
	if res.OK || res.Price != 0 {
		t.Errorf("这次应该不更新指数，实际 OK=%v、指数 = %s", res.OK, fmtBTC(res.Price))
	}
	wantVerdicts(t, res, verdicts...)
}

func wantVerdicts(t *testing.T, res price.IndexResult, want ...price.Verdict) {
	t.Helper()
	got := make([]price.Verdict, len(res.Sources))
	for i, s := range res.Sources {
		got[i] = s.Verdict
	}
	if !slices.Equal(got, want) {
		t.Errorf("各个来源的结局 = %v，应该是 %v", got, want)
	}
}

func fmtMark(m price.MarkResult) string {
	return fmt.Sprintf("{标记价格 %s，P1 %s，P2 %s，P3 %s}", fmtBTC(m.Price), fmtBTC(m.P1), fmtBTC(m.P2), fmtBTC(m.P3))
}

// mustPanic 检查 f 会 panic。
func mustPanic(t *testing.T, name string, f func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Errorf("%s：应该 panic", name)
		}
	}()
	f()
}
